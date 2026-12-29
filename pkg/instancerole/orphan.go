package instancerole

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"

	"github.com/spore-host/spawn/pkg/servicetags"
)

// An orphaned profile (spawn#1739) is a per-task instance profile whose
// same-name role is gone: an earlier teardown or cleanup deleted the role
// and not the profile. Nothing else deletes one, since Sweep lists roles.
//
// Its CreateDate cannot show it is unused. Profile names are deterministic,
// and pkg/aws.CreateOrGetInstanceProfile reuses an empty profile of the
// name it wants and puts the role back in it (#1318), so a profile made a
// month ago may be what a launch is reusing now. So every launch writes
// LastLaunchTagKey on the profile when it creates or reuses it, before it
// puts the role back, and the grace counts from that tag.
//
// Deleting one is safe against a launch reusing it because of three things
// together:
//
//   - DeleteOrphan never takes a role out of the profile, and IAM refuses
//     to delete a profile that holds a role (DeleteConflict). A launch that
//     has put its role back cannot lose the profile.
//   - Right before the delete, InspectOrphan reads the role (a reusing
//     launch creates it first), then the profile (its stamp, and whether a
//     role is back in it), the same order a launch writes them in, so each
//     read sees what a launch had written by then. The caller reads the
//     instances again before that.
//   - The grace: a profile a launch stamped within Grace is left.
//
// One race is left, and nothing fences it today. A launch that found the
// profile before that last read, and writes its role and stamp after it,
// fails at AddRoleToInstanceProfile (NoSuchEntity) once the delete has run.
// It fails loudly and launches nothing; the next launch makes the profile
// again. The lifecycle lease does not cover it: `spawn teardown --mode reap`
// runs with an in-process stand-in for the shared-account lease, which
// coordinates with no other process (spawn#1654), and the reaper's
// account-idle sweep only reports.

// LastLaunchTagKey is the tag pkg/aws.CreateOrGetInstanceProfile writes on
// an instance profile each time a launch creates or reuses it: the launch's
// time, as FormatLastLaunch writes it. The orphan grace counts from it.
// Literal, as ManagedTagKey is: the writer and every reader name this key.
const LastLaunchTagKey = "spawn:last-launch"

// FormatLastLaunch is t as LastLaunchTagKey's value: RFC 3339, UTC, to the
// second.
func FormatLastLaunch(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// Reasons an orphaned profile is kept, beyond the per-task rule's.
const (
	// KeepOrphanUnstamped: no LastLaunchTagKey. A spawn older than the tag
	// made the profile or last launched with it, so nothing shows when a
	// launch last reused it. It is kept, and reported, rather than judged by
	// its CreateDate (OrphanDecision.Unproven).
	KeepOrphanUnstamped = "its role is gone, and it has no " + LastLaunchTagKey +
		" stamp (spawn writes one at every launch since spawn#1739), so nothing shows that no launch is reusing it; left until a launch stamps it"
	// KeepOrphanStampUnreadable: its LastLaunchTagKey is not a time
	// (OrphanDecision.Unproven).
	KeepOrphanStampUnreadable = "its role is gone, and its " + LastLaunchTagKey +
		" stamp is not a time, so nothing shows that no launch is reusing it; left until a launch stamps it"
	// KeepOrphanHoldsRolePrefix opens the reason a profile holding a role is
	// kept: a launch has put one back. "it holds role spawn-instance-abc".
	KeepOrphanHoldsRolePrefix = "it holds role "
	// KeepOrphanRoleBack: its same-name role exists again, which a launch
	// reusing the profile creates before anything else.
	KeepOrphanRoleBack = "its role exists again: a launch with the same policies is reusing it"
	// KeepPoolProfileUnmatched is KeepPoolUnmatched for a pool's profile.
	KeepPoolProfileUnmatched = "pool profile's spawn:pool-run-id tag does not match its name"
)

// ErrProfileGone is wrapped when the instance profile does not exist.
var ErrProfileGone = errors.New("the instance profile does not exist")

// ErrProfileHoldsRole is wrapped when IAM refuses to delete the profile
// because a role is in it (DeleteConflict): a launch put one back after the
// last read.
var ErrProfileHoldsRole = errors.New("IAM reports a role in it")

// OrphanFacts is what DecideOrphan needs about an instance profile whose
// same-name role is gone.
type OrphanFacts struct {
	Name string
	// Tags are the profile's.
	Tags map[string]string
	// Roles are the roles in the profile now.
	Roles []string
	// InUse: some instance in a live state has the profile attached.
	InUse bool
	// ReferencedBy: the deferred launchers that will launch with it
	// (References.For).
	ReferencedBy []string
}

// OrphanDecision is DecideOrphan's answer.
type OrphanDecision struct {
	// Delete: every condition holds.
	Delete bool
	// Reason is why it is kept, or, when Delete, why it may go.
	Reason string
	// Wait: kept only because a launch stamped it within Grace. A later
	// teardown deletes it. Every other keep lasts until what it names
	// changes.
	Wait bool
	// Unproven: kept because its LastLaunchTagKey, missing or not a time,
	// cannot show that no launch is reusing it. Nothing is seen using it
	// either, so it is kept as unproven, not as in use, until a launch
	// stamps it.
	Unproven bool
}

// DecideOrphan decides an instance profile whose same-name role is gone,
// by every condition of DecideWith that does not need the role, and the
// grace from LastLaunchTagKey in place of the role's age and last use. The
// profile's own CreateDate counts for nothing (see the package's orphan
// notes). It never deletes a pre-#1319 pool profile.
func DecideOrphan(f OrphanFacts, now time.Time) OrphanDecision {
	keep := func(why string) OrphanDecision { return OrphanDecision{Reason: why} }
	switch {
	case f.Name == SharedRoleName || f.Name == SharedProfileName:
		return keep(KeepShared)
	case servicetags.IsService(f.Tags):
		return keep(KeepService)
	case !IsCandidate(f.Name):
		return keep(KeepNotPerTask)
	case otherOwner(f.Tags) != "":
		return keep(keepOtherTool(otherOwner(f.Tags)))
	case strings.HasPrefix(f.Name, PoolWorkerPrefix) && !poolRoleMatches(f.Name, f.Tags):
		return keep(KeepPoolProfileUnmatched)
	case f.Tags[ManagedTagKey] != ManagedTagValue:
		return keep(KeepProfileUntagged)
	case len(f.Roles) > 0:
		return keep(KeepOrphanHoldsRolePrefix + strings.Join(f.Roles, ", "))
	case f.InUse:
		return keep(KeepInUse)
	case len(f.ReferencedBy) > 0:
		return keep(KeepReferencedPrefix + strings.Join(f.ReferencedBy, ", "))
	}
	v, ok := f.Tags[LastLaunchTagKey]
	if !ok {
		return OrphanDecision{Unproven: true, Reason: KeepOrphanUnstamped}
	}
	last, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return OrphanDecision{Unproven: true, Reason: KeepOrphanStampUnreadable}
	}
	stamp := LastLaunchTagKey + "=" + FormatLastLaunch(last)
	if now.Sub(last) < Grace {
		// A stamp in the future (a launch's clock ahead of this one) is
		// inside the grace too.
		return OrphanDecision{Wait: true, Reason: fmt.Sprintf("its role is gone, but a launch used it within the 24h grace (%s); "+
			"a later teardown deletes it after %s", stamp, FormatLastLaunch(last.Add(Grace)))}
	}
	return OrphanDecision{Delete: true, Reason: "its role is gone, and no launch has used it within the 24h grace (" + stamp + ")"}
}

// InspectOrphan reads the instance profile name and its same-name role, and
// decides the profile with DecideOrphan: for a caller that is to delete a
// profile it found orphaned (pkg/teardown, spawn#1739), at its re-check and
// again right before the delete. The role is read first, then the profile,
// the same order a reusing launch writes them in (the role, the stamp, the
// role back in the profile): a launch whose role is there by the first read
// shows in it, and one whose stamp or role is back by the second shows in
// that. One that writes its role after the first read and its stamp after
// the second shows in neither; that is the race the package note leaves.
// A role that exists again is kept
// (KeepOrphanRoleBack). A profile that does not exist wraps ErrProfileGone.
// References that CollectReferences did not produce are refused
// (ErrReferencesNotCollected) before anything is read.
func InspectOrphan(ctx context.Context, api API, name string, inUse map[string]bool, refs References, now time.Time) (OrphanDecision, error) {
	if !refs.collected {
		return OrphanDecision{}, ErrReferencesNotCollected
	}
	_, err := api.GetRole(ctx, &iam.GetRoleInput{RoleName: aws.String(name)})
	switch {
	case err == nil:
		return OrphanDecision{Reason: KeepOrphanRoleBack}, nil
	case !isNoSuchEntity(err):
		return OrphanDecision{}, fmt.Errorf("get role: %w", err)
	}
	prof, err := api.GetInstanceProfile(ctx, &iam.GetInstanceProfileInput{InstanceProfileName: aws.String(name)})
	switch {
	case isNoSuchEntity(err):
		return OrphanDecision{}, fmt.Errorf("get instance profile %s: %w", name, ErrProfileGone)
	case err != nil:
		return OrphanDecision{}, fmt.Errorf("get instance profile: %w", err)
	case prof.InstanceProfile == nil:
		return OrphanDecision{}, errors.New("get instance profile: empty response")
	}
	f := OrphanFacts{Name: name, Tags: tagMap(prof.InstanceProfile.Tags), InUse: inUse[name], ReferencedBy: refs.For(name)}
	for _, r := range prof.InstanceProfile.Roles {
		f.Roles = append(f.Roles, aws.ToString(r.RoleName))
	}
	return DecideOrphan(f, now), nil
}

// DeleteOrphan deletes the instance profile name, which InspectOrphan has
// just allowed. It never takes a role out of the profile first, unlike
// Delete and pkg/aws's cleanup: IAM refuses to delete a profile that holds
// a role, and that refusal (ErrProfileHoldsRole) is what keeps a profile a
// launch has just put its role back in. A profile already gone wraps
// ErrProfileGone.
func DeleteOrphan(ctx context.Context, api API, name string) error {
	_, err := api.DeleteInstanceProfile(ctx, &iam.DeleteInstanceProfileInput{InstanceProfileName: aws.String(name)})
	var conflict *iamtypes.DeleteConflictException
	switch {
	case err == nil:
		return nil
	case isNoSuchEntity(err):
		return fmt.Errorf("delete instance profile %s: %w", name, ErrProfileGone)
	case errors.As(err, &conflict):
		return fmt.Errorf("delete instance profile %s: %w: %w", name, ErrProfileHoldsRole, err)
	}
	return fmt.Errorf("delete instance profile %s: %w", name, err)
}
