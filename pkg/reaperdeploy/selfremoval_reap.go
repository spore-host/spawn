package reaperdeploy

import (
	"context"
	"errors"
	"fmt"
	"strings"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/eventbridge"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/s3"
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
	// ResultStopped: the heartbeat failed before one of its calls.
	ResultStopped = "stopped"
	// ResultNotRun: an earlier step stopped the run.
	ResultNotRun = "not-run"
	// ResultKept: the plan keeps it (HowKept), so nothing is called.
	ResultKept = "kept"
)

// SelfRemovalResult is one step of the plan, as it was carried out.
type SelfRemovalResult struct {
	SelfRemovalStep
	Result string
	// Err is why it failed or stopped, or, for ResultNotRun, what stopped
	// the run.
	Err error
}

// SelfRemovalRun is what CarryOutSelfRemoval did: a result for every step
// of the plan, in its order.
type SelfRemovalRun struct {
	Results []SelfRemovalResult
	// Committed: a one-shot job exists, so the function, its role and its
	// log group go at the jobs' times whatever else the run did. The point
	// of no return.
	Committed bool
	// Stopped is what stopped the run before the commit: a step that failed
	// or was refused, or a heartbeat that failed (errors.Is it
	// lifecycle.ErrLeaseLost for a lease a creator took). Nothing of the
	// removal is pending then, and the rules still invoke the reaper.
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

// FailedAfterCommit are the steps that failed once the jobs existed: the
// run went on past them, and what they remove is left (a remove-permission
// excepted: the statement goes with the function).
func (r *SelfRemovalRun) FailedAfterCommit() []SelfRemovalResult {
	if !r.Committed {
		return nil
	}
	var out []SelfRemovalResult
	for _, s := range r.Results {
		if s.Result == ResultFailed {
			out = append(out, s)
		}
	}
	return out
}

// heartbeatError is a heartbeat that stopped a step before a call.
type heartbeatError struct{ err error }

func (e heartbeatError) Error() string { return "heartbeat: " + e.err.Error() }
func (e heartbeatError) Unwrap() error { return e.err }

// ruleTargetID is the id Deploy gives the function's target on each rule.
const ruleTargetID = "reaper"

// CarryOutSelfRemoval carries out p, which PlanSelfRemoval made in this run,
// step by step in its order, with beat (the global lease's heartbeat,
// lifecycle.Lease.Step) before every call that changes anything. Every step
// is idempotent: not found is success for a delete, a ConflictException for
// a create, so a later run that plans again redoes them.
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
//   - After the commit (the other jobs, then the rules' targets, the rules
//     and the invoke permissions), every step is attempted whatever an
//     earlier one did, and a failed heartbeat stops no step: stopping would
//     leave the rules invoking a function the jobs delete, with no run left to
//     remove them. None of these steps touches anything spawn's creators use,
//     which is what the lease fences. What fails is recorded
//     (FailedAfterCommit) for `spawn reaper teardown`.
//
// It acts only on what the plan names as the reaper's own (ownStep), and
// never on a step the plan keeps: a bucket the plan keeps (untagged, tagged
// spore-host:role=service, or gone) is never read or touched here.
func (d *Deployer) CarryOutSelfRemoval(ctx context.Context, p *SelfRemovalPlan, beat func(ctx context.Context, step string) error) *SelfRemovalRun {
	run := &SelfRemovalRun{}
	heartbeat := func(what string) error {
		if beat == nil || run.HeartbeatErr != nil {
			return nil
		}
		err := beat(ctx, "self-removal: "+what)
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
		default:
			already, err := d.selfRemovalStep(ctx, p, st, heartbeat)
			var hb heartbeatError
			switch {
			case errors.As(err, &hb):
				r.Result, r.Err = ResultStopped, err
			case err != nil:
				r.Result, r.Err = ResultFailed, err
			case already:
				r.Result = ResultAlready
			default:
				r.Result = ResultDone
			}
			if err == nil && st.How == HowOneShot {
				run.Committed = true
			}
			if err != nil && !run.Committed {
				run.Stopped = err
			}
		}
		run.Results = append(run.Results, r)
	}
	return run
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
		return false, errors.New("reaperdeploy: self-removal refused: " + why)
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
