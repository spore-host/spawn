package reaperdeploy

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/eventbridge"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/scheduler"
	libtags "github.com/spore-host/libs/tags"
)

// Carrying out the self-hosted reaper's removal of itself
// (REAPER_SELF_REMOVAL=reap, spawn#1761; leave-no-trace
// spore-host/spore-host#752). PlanSelfRemoval makes the plan, in the order
// below; CarryOutSelfRemoval runs it.

// What became of a step of the plan as CarryOutSelfRemoval ran it.
const (
	// ResultDone: its calls succeeded.
	ResultDone = "done"
	// ResultAlready: what it deletes was not there, or what it creates was
	// there already (not found, a ConflictException): success.
	ResultAlready = "already"
	// ResultFailed: a call failed, or the step was refused (not the
	// reaper's own, or the bucket no longer spawn's to empty).
	ResultFailed = "failed"
	// ResultStopped: the heartbeat failed before one of its calls, or the
	// invocation had too little time left to create the first job
	// (ErrSelfRemovalOutOfTime).
	ResultStopped = "stopped"
	// ResultUncertain: the first job's create failed, and whether the job
	// exists could not be told; the run went on as if it did
	// (resolveOneShot).
	ResultUncertain = "uncertain"
	// ResultNotRun: an earlier step stopped the run.
	ResultNotRun = "not-run"
	// ResultKept: the plan keeps it (HowKept), so nothing is called.
	ResultKept = "kept"
)

// SelfRemovalResult is one step of the plan, as it was carried out.
type SelfRemovalResult struct {
	SelfRemovalStep
	Result string
	// Err is why it failed, stopped or is uncertain, or, for ResultNotRun,
	// what stopped the run.
	Err error
	// Note is how the first job's create was settled when its call failed
	// and the job was found there after all (resolveOneShot).
	Note string
}

// SelfRemovalRun is what CarryOutSelfRemoval did: a result for every step
// of the plan, in its order.
type SelfRemovalRun struct {
	Results []SelfRemovalResult
	// Committed: a one-shot job exists, or may (ResultUncertain), so the
	// function, its role and its log group go at the jobs' times whatever
	// else the run did. The point of no return.
	Committed bool
	// Stopped is what stopped the run before the commit: a step that failed
	// or was refused, a heartbeat that failed (errors.Is it
	// lifecycle.ErrLeaseLost for a lease a creator took), or too little of
	// the invocation left (ErrSelfRemovalOutOfTime). Nothing of the removal
	// is pending then, and the rules still invoke the reaper.
	Stopped error
	// HeartbeatErr is a heartbeat that failed after the commit, which did not
	// stop the run.
	HeartbeatErr error
}

// Count counts the steps with result.
func (r *SelfRemovalRun) Count(result string) int {
	n := 0
	for _, s := range r.Results {
		if s.Result == result {
			n++
		}
	}
	return n
}

// FailedAfterCommit are the steps that failed once the jobs existed, or
// whose job may not exist (ResultUncertain): the run went on past them, and
// what they remove may be left (a remove-permission excepted: the statement
// goes with the function).
func (r *SelfRemovalRun) FailedAfterCommit() []SelfRemovalResult {
	if !r.Committed {
		return nil
	}
	var out []SelfRemovalResult
	for _, s := range r.Results {
		if s.Result == ResultFailed || s.Result == ResultUncertain {
			out = append(out, s)
		}
	}
	return out
}

// SelfRemovalLimits bound a removal's calls (spawn#1761). A zero duration
// is no bound.
type SelfRemovalLimits struct {
	// PreCommit bounds the steps up to and including the first job, and
	// PostCommit the steps after it, each on a context of its own, made
	// when its phase starts: however long the first phase took, the steps
	// after the point of no return have all of PostCommit. Both are
	// detached from the cancellation of CarryOutSelfRemoval's ctx (keeping
	// its values), so a run cancelled mid-way does not stop the second
	// phase halfway; the invocation's own end is what Left guards.
	PreCommit, PostCommit time.Duration
	// Resolve bounds each call that settles whether the first job exists
	// after its create failed (resolveOneShot), each on a fresh context.
	Resolve time.Duration
	// Left, when set, is how much of the invocation is left. The first job
	// is created only while it covers what must follow it (2*Resolve +
	// PostCommit); otherwise the run stops before the point of no return
	// (ErrSelfRemovalOutOfTime).
	Left func() time.Duration
}

// ErrSelfRemovalOutOfTime stops a run before its first job: the invocation
// has less left than the steps after the point of no return are given.
var ErrSelfRemovalOutOfTime = errors.New("reaperdeploy: self-removal: too little of the invocation is left for the steps after the first job")

// errSelfRemovalRefused is a step that is not the reaper's own (ownStep):
// refused before any call.
var errSelfRemovalRefused = errors.New("reaperdeploy: self-removal refused")

// heartbeatError is a heartbeat that stopped a step before a call.
type heartbeatError struct{ err error }

func (e heartbeatError) Error() string { return "heartbeat: " + e.err.Error() }
func (e heartbeatError) Unwrap() error { return e.err }

// ruleTargetID is the id Deploy gives the function's target on each rule.
const ruleTargetID = "reaper"

// withBudget is ctx bounded by d, or merely cancellable for d <= 0.
func withBudget(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if d <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, d)
}

// phaseBudget is the context of the run's current phase: each phase's budget
// starts from base, never from the phase before it.
type phaseBudget struct {
	base   context.Context
	ctx    context.Context
	cancel context.CancelFunc
}

// start ends the current phase, if any, and starts one of d from base.
func (b *phaseBudget) start(d time.Duration) {
	b.end()
	b.ctx, b.cancel = withBudget(b.base, d)
}

// end cancels the current phase's context.
func (b *phaseBudget) end() {
	if b.cancel != nil {
		b.cancel()
	}
}

// CarryOutSelfRemoval carries out p, which PlanSelfRemoval made in this run,
// step by step in its order, with beat (the global lease's heartbeat,
// lifecycle.Lease.Step) before every call that changes anything, within lim.
// Every step is idempotent: not found is success for a delete, a
// ConflictException for a create, so a later run that plans again redoes
// them.
//
// The order and the failure rule are one design (spawn#1761). The first
// one-shot job created is the point of no return: from then on the function
// is deleted at +2m (FunctionOffset), long before the schedule's next run
// (rate(10 minutes) by default), and the reaper's role may not delete a job
// (TestTheReaperCannotDeleteItself), so no later run can resume, nor this
// one undo it. So that a run that stops part-way never leaves the function
// without the jobs that delete it, nor the jobs without a reaper that has
// stopped being invoked:
//
//   - Before the commit (the artifact bucket, the schedule group, the first
//     job), a step that fails or is refused, or a heartbeat that fails (a
//     creator took the lease), stops the run, and nothing after it is
//     called. No job exists then, and the rules, untouched, still invoke the
//     reaper, which stays; the caller releases the global lease, so the
//     removal is planned again a grace later. The bucket comes first because
//     it is the one step a reaper that stays does not need, and the one most
//     likely to fail for a reason of its moment (an object written since the
//     plan, a refused delete); a reaper that stays after it simply has no
//     bucket until its next deploy makes one.
//   - The first job is created only while the invocation has the time the
//     steps after it need (lim.Left), and a create of it that fails is
//     settled before the run counts as uncommitted (resolveOneShot): a
//     create Scheduler carried out but whose answer was lost (a timeout, a
//     deadline, a dropped connection) leaves a job that deletes the
//     function, and a run that stopped there would leave both rules
//     invoking a function that is gone. When it cannot be told, the run
//     goes on as if the job existed.
//   - After the commit (the other jobs, then the rules' targets, the rules
//     and the invoke permissions), on a budget of their own, every step is
//     attempted whatever an earlier one did, and a failed heartbeat stops
//     no step: stopping would leave the rules invoking a function the jobs
//     delete, with no run left to remove them. None of these steps touches
//     anything spawn's creators use, which is what the lease fences. What
//     fails is recorded (FailedAfterCommit) for `spawn reaper teardown`.
//
// It acts only on what the plan names as the reaper's own (ownStep), and
// never on a step the plan keeps: a bucket the plan keeps (untagged, tagged
// spore-host:role=service, or gone) is never read or touched here.
func (d *Deployer) CarryOutSelfRemoval(ctx context.Context, p *SelfRemovalPlan, beat func(ctx context.Context, step string) error, lim SelfRemovalLimits) *SelfRemovalRun {
	run := &SelfRemovalRun{}
	base := context.WithoutCancel(ctx)
	phase := &phaseBudget{base: base}
	phase.start(lim.PreCommit)
	defer phase.end()
	commit := func() {
		if run.Committed {
			return
		}
		run.Committed = true
		phase.start(lim.PostCommit)
	}
	heartbeat := func(what string) error {
		if beat == nil || run.HeartbeatErr != nil {
			return nil
		}
		err := beat(phase.ctx, "self-removal: "+what)
		if err != nil && run.Committed {
			run.HeartbeatErr = err
			return nil
		}
		if err != nil {
			return heartbeatError{err}
		}
		return nil
	}
	for _, st := range p.Steps {
		r := SelfRemovalResult{SelfRemovalStep: st}
		switch {
		case st.How == HowKept:
			r.Result = ResultKept
		case run.Stopped != nil:
			r.Result, r.Err = ResultNotRun, run.Stopped
		case st.How == HowOneShot && !run.Committed && lim.Left != nil && lim.Left() < 2*lim.Resolve+lim.PostCommit:
			r.Result = ResultStopped
			r.Err = fmt.Errorf("%w: %s left, and they are given %s", ErrSelfRemovalOutOfTime,
				lim.Left().Round(time.Second), (2*lim.Resolve + lim.PostCommit).Round(time.Second))
			run.Stopped = r.Err
		default:
			already, err := d.selfRemovalStep(phase.ctx, p, st, heartbeat)
			var hb heartbeatError
			switch {
			case errors.As(err, &hb):
				r.Result, r.Err = ResultStopped, err
			case err != nil && st.How == HowOneShot && !run.Committed && !errors.Is(err, errSelfRemovalRefused) && !errors.Is(err, errNoScheduler):
				// The first job's create failed: settled before the run
				// counts as uncommitted. The retry's heartbeat is on the
				// retry's own context, as the phase's may be what ended
				// the create.
				exists, known, how, hbErr := d.resolveOneShot(base, p, *st.Job, lim.Resolve, func(bctx context.Context) error {
					if beat == nil {
						return nil
					}
					if err := beat(bctx, "self-removal: create one-shot "+st.Name+" again"); err != nil {
						return heartbeatError{err}
					}
					return nil
				})
				switch {
				case exists && known:
					r.Result, r.Note, err = ResultDone, fmt.Sprintf("the create answered %v; %s", err, how), nil
				case exists:
					r.Result, r.Err, err = ResultUncertain, fmt.Errorf("the create answered %w; %s", err, how), nil
				case hbErr != nil:
					r.Result, r.Err = ResultStopped, fmt.Errorf("%w; the create answered %v; %s", hbErr, err, how)
					err = r.Err
				default:
					r.Result, r.Err = ResultFailed, fmt.Errorf("%w; %s", err, how)
					err = r.Err
				}
				if err == nil && hbErr != nil {
					// The job exists, or may: the commit stands, and the
					// heartbeat that failed is recorded as one after it.
					run.HeartbeatErr = errors.Unwrap(hbErr)
				}
			case err != nil:
				r.Result, r.Err = ResultFailed, err
			case already:
				r.Result = ResultAlready
			default:
				r.Result = ResultDone
			}
			if err == nil && st.How == HowOneShot {
				commit()
			}
			if err != nil && !run.Committed {
				run.Stopped = err
			}
		}
		run.Results = append(run.Results, r)
	}
	return run
}

// resolveOneShot settles whether job j exists after its create failed: the
// first job, whose create is the point of no return, so that a create
// Scheduler carried out but whose answer was lost is not taken for one that
// failed. It retries the create once (made now, or a ConflictException: it
// is there), after a heartbeat (beat), as every write is; and else, or when
// that heartbeat fails (hbErr: no write then), reads the job
// (scheduler:GetSchedule: there, or not found), each call on a fresh
// context of budget. exists is true when the job is there, and also when
// that cannot be told (known false): the run then goes on as if it were, as
// a reaper left existing but no longer invoked is the lesser harm (`spawn
// reaper teardown` finds it, and the run logs it), while rules left
// invoking a function a job deleted would fail on every event, with no
// reaper left to remove them. A create still in flight when the read finds
// no job is the one case this cannot see.
func (d *Deployer) resolveOneShot(ctx context.Context, p *SelfRemovalPlan, j OneShot, budget time.Duration, beat func(context.Context) error) (exists, known bool, how string, hbErr error) {
	var err error
	rctx, cancel := withBudget(context.WithoutCancel(ctx), budget)
	if hbErr = beat(rctx); hbErr != nil {
		cancel()
		err = fmt.Errorf("not retried: %w", hbErr)
	} else {
		var already bool
		already, err = createOneShot(rctx, d.Scheduler, j, TeardownInvokeRoleARN(p.AccountID))
		cancel()
		switch {
		case err == nil && already:
			return true, true, "a retry of the create found the job there (ConflictException)", nil
		case err == nil:
			return true, true, "a retry of the create made the job", nil
		}
	}
	gctx, cancel := withBudget(context.WithoutCancel(ctx), budget)
	defer cancel()
	_, gerr := d.Scheduler.GetSchedule(gctx, &scheduler.GetScheduleInput{
		Name: awssdk.String(j.Name), GroupName: awssdk.String(TeardownScheduleGroup),
	})
	switch {
	case gerr == nil:
		return true, true, fmt.Sprintf("a retry of the create failed (%v), and GetSchedule found the job there", err), hbErr
	case isNotFound(gerr):
		return false, true, fmt.Sprintf("a retry of the create failed too (%v), and GetSchedule does not find the job", err), hbErr
	}
	return true, false, fmt.Sprintf("a retry of the create failed (%v), and GetSchedule could not tell whether the job exists (%v), "+
		"so the run goes on as if it did", err, gerr), hbErr
}

// ownStep says why st is not one of the reaper's own steps in p ("" when it
// is): the artifact bucket the plan names, the teardown schedule group and
// its fixed jobs, and the reaper's two rules and their two statements on
// its function, each by its exact name and ARN in the plan's account and
// region.
func ownStep(p *SelfRemovalPlan, st SelfRemovalStep) string {
	ownRule := st.Name == RuleName || st.Name == InstanceEventRuleName
	switch st.Step {
	case "delete-artifact-bucket":
		if st.Name == "" || st.Name != p.Bucket.Name || st.Resource != "arn:aws:s3:::"+st.Name {
			return fmt.Sprintf("bucket %q is not the artifact bucket the plan names (%q)", st.Name, p.Bucket.Name)
		}
	case "create-schedule-group":
		if st.Name != TeardownScheduleGroup || st.Resource != TeardownScheduleGroupARN(p.Region, p.AccountID) {
			return fmt.Sprintf("schedule group %q is not %s", st.Name, TeardownScheduleGroup)
		}
	case "one-shot":
		if st.Job == nil || st.Job.Name != st.Name || !ownJob(st.Name) {
			return fmt.Sprintf("job %q is not one of the self-removal's", st.Name)
		}
	case "remove-target", "delete-rule":
		if !ownRule || st.Resource != ruleARN(p.Region, p.AccountID, st.Name) {
			return fmt.Sprintf("rule %q (%s) is not one of the reaper's", st.Name, st.Resource)
		}
	case "remove-permission":
		if !ownRule || st.Resource != FunctionARN(p.Region, p.AccountID) {
			return fmt.Sprintf("statement %q on %s is not one of the reaper's", st.Name, st.Resource)
		}
	default:
		return fmt.Sprintf("no such step %q", st.Step)
	}
	return ""
}

func ownJob(name string) bool {
	switch name {
	case JobFunctionDelete, JobRoleInline, JobRoleManaged, JobRole, JobLogGroup:
		return true
	}
	return false
}

// selfRemovalStep carries out one step. already reports success with nothing
// to do.
func (d *Deployer) selfRemovalStep(ctx context.Context, p *SelfRemovalPlan, st SelfRemovalStep, heartbeat func(string) error) (already bool, err error) {
	if why := ownStep(p, st); why != "" {
		return false, fmt.Errorf("%w: %s", errSelfRemovalRefused, why)
	}
	switch st.Step {
	case "delete-artifact-bucket":
		return d.deleteOwnArtifactBucket(ctx, p, st.Name, heartbeat)
	case "create-schedule-group":
		if err := heartbeat("create schedule group " + st.Name); err != nil {
			return false, err
		}
		return createTeardownGroup(ctx, d.Scheduler, p.Version, p.Region)
	case "one-shot":
		if err := heartbeat("create one-shot " + st.Name); err != nil {
			return false, err
		}
		return createOneShot(ctx, d.Scheduler, *st.Job, TeardownInvokeRoleARN(p.AccountID))
	case "remove-target":
		if err := heartbeat("remove the target of rule " + st.Name); err != nil {
			return false, err
		}
		out, err := d.Events.RemoveTargets(ctx, &eventbridge.RemoveTargetsInput{Rule: awssdk.String(st.Name), Ids: []string{ruleTargetID}})
		switch {
		case isNotFound(err):
			return true, nil
		case err != nil:
			return false, fmt.Errorf("remove the target of rule %s: %w", st.Name, err)
		case out != nil && out.FailedEntryCount > 0:
			// The call succeeded, but the target is still there: the rule
			// still invokes the reaper.
			why := "unknown"
			if len(out.FailedEntries) > 0 {
				e := out.FailedEntries[0]
				why = awssdk.ToString(e.ErrorCode) + ": " + awssdk.ToString(e.ErrorMessage)
			}
			return false, fmt.Errorf("remove the target of rule %s: %d entry failed: %s", st.Name, out.FailedEntryCount, why)
		}
		return false, nil
	case "delete-rule":
		if err := heartbeat("delete rule " + st.Name); err != nil {
			return false, err
		}
		// DeleteRule answers success for a rule that is not there.
		_, err := d.Events.DeleteRule(ctx, &eventbridge.DeleteRuleInput{Name: awssdk.String(st.Name)})
		switch {
		case isNotFound(err):
			return true, nil
		case err != nil:
			return false, fmt.Errorf("delete rule %s: %w", st.Name, err)
		}
		return false, nil
	case "remove-permission":
		if err := heartbeat("remove invoke permission " + st.Name); err != nil {
			return false, err
		}
		_, err := d.Lambda.RemovePermission(ctx, &lambda.RemovePermissionInput{
			FunctionName: awssdk.String(FunctionName), StatementId: awssdk.String(st.Name),
		})
		switch {
		case isNotFound(err):
			return true, nil
		case err != nil:
			return false, fmt.Errorf("remove invoke permission %s from %s: %w", st.Name, FunctionName, err)
		}
		return false, nil
	}
	return false, fmt.Errorf("reaperdeploy: self-removal: no way to carry out step %q", st.Step)
}

// deleteOwnArtifactBucket empties and deletes the artifact bucket the plan
// names, by the rules of the plan (spawnsBucket: tagged
// spore-host:managed-by=spawn and not spore-host:role=service; nothing but
// ttl-reaper/ objects), read again right before the deletes, so that a
// bucket someone wrote into or re-tagged since the plan is refused, not
// emptied. Only its ttl-reaper/ objects are deleted, one at a time, each
// after a heartbeat, and then the bucket. A bucket already gone is success.
func (d *Deployer) deleteOwnArtifactBucket(ctx context.Context, p *SelfRemovalPlan, bucket string, heartbeat func(string) error) (already bool, err error) {
	b, err := d.inspectArtifactBucket(ctx, bucket)
	switch {
	case err != nil:
		return false, fmt.Errorf("refused: %w", err)
	case !b.Exists:
		return true, nil
	case b.TagErr != nil:
		return false, fmt.Errorf("refused: the tags of bucket %s could not be read again: %w", bucket, b.TagErr)
	case !b.Tagged:
		return false, fmt.Errorf("refused: bucket %s is no longer tagged %s=%s (or is tagged %s=%s)",
			bucket, libtags.ManagedBy, libtags.ToolSpawn, libtags.Role, libtags.RoleService)
	}
	for _, k := range b.Keys {
		if !strings.HasPrefix(k, artifactKeyPrefix) {
			// inspectArtifactBucket refuses such a bucket; this is the one
			// prefix the reaper's role may delete in.
			return false, fmt.Errorf("refused: bucket %s holds %q", bucket, k)
		}
		if err := heartbeat("delete s3://" + bucket + "/" + k); err != nil {
			return false, err
		}
		if _, err := d.S3.DeleteObject(ctx, &s3.DeleteObjectInput{
			Bucket: awssdk.String(bucket), Key: awssdk.String(k), ExpectedBucketOwner: awssdk.String(p.AccountID),
		}); err != nil && !isNoSuchBucket(err) {
			return false, fmt.Errorf("delete s3://%s/%s: %w", bucket, k, err)
		}
	}
	if err := heartbeat("delete bucket " + bucket); err != nil {
		return false, err
	}
	if _, err := d.S3.DeleteBucket(ctx, &s3.DeleteBucketInput{
		Bucket: awssdk.String(bucket), ExpectedBucketOwner: awssdk.String(p.AccountID),
	}); err != nil {
		if isNoSuchBucket(err) {
			return true, nil
		}
		return false, fmt.Errorf("delete bucket %s: %w", bucket, err)
	}
	return false, nil
}
