package aws

import (
	"errors"
	"fmt"
	"strings"

	"github.com/spore-host/spawn/pkg/instancerole"
)

// Role names a caller may not give CreateOrGetInstanceProfile (#1763).
//
// CreateOrGetInstanceProfile creates the role it is given or, when a role of
// that name exists, writes the caller's policies onto it (updateInlinePolicy),
// with the spored baseline and SSM, and makes an instance profile of the same
// name. So the name a caller passes decides whose role is rewritten. Two
// families of names are spawn's own, and naming one rewrites a role that other
// launches use:
//
//   - spored-* (SporedNamePrefix): the shared default identity,
//     spored-instance-role in spored-instance-profile, which every launch that
//     names no IAM runs on (SetupSporedIAMRole). `--iam-role
//     spored-instance-role --iam-policy …` wrote that launch's grants onto the
//     role every spored instance in the account uses, and made a second profile
//     named spored-instance-role. Teardown then keeps the role, because those
//     policies are not spored's (pkg/teardown, "The shared role"), and it has to
//     be cleaned up by hand. The whole prefix is reserved, not the one name:
//     spawn names the shared identity and its policies spored-*.
//     CreateOrGetInstanceProfile refuses the prefix itself, so no caller
//     reaches IAM with such a name: not a CLI path, a sweep's recorded
//     --iam-role on resume, lagotto's watch iam_role, or an SDK caller.
//
//   - spawn-instance-* (instancerole.NamePrefix): the roles spawn names itself.
//     spawn-instance-<hash> is shared by every launch with the same policies,
//     spawn-instance-pool-<hash> by a pool's workers, spawn-instance-app by
//     every app (and the certificate bucket's policy names it), and
//     spawn-instance-nested-* is the nested-spawn role. Naming one with
//     --iam-role rewrites the grants of the launches, pool or apps it belongs
//     to. A role a user names is also meant to stay theirs: pkg/instancerole
//     leaves "a role a user named with --iam-role" alone because "it does not
//     carry the prefix", and a profile in this family is stamped at launch and
//     deleted by the idle-role sweep once it has been unused for a day.
//     CheckCallerRoleName refuses the prefix wherever a name a user wrote
//     reaches the call. CreateOrGetInstanceProfile cannot refuse it, because
//     spawn's own pool and app roles reach it by those names.
//
// IAM names are not distinguished by case: GetRole and PutRolePolicy with
// "Spored-Instance-Role" find spored-instance-role. So both prefixes are
// matched without regard to case.

// SporedNamePrefix is the prefix of the shared spored identity's names
// (SporedRoleName, SporedInstanceProfileName) and its policies.
const SporedNamePrefix = "spored-"

// ErrSporedRoleReserved is the refusal of a spored-* name as a role spawn
// would create or write policies onto. Every such refusal wraps it.
var ErrSporedRoleReserved = errors.New("the " + SporedNamePrefix + "* role names are reserved for spawn's shared spored identity")

// ErrSpawnInstanceRoleReserved is the refusal of a spawn-instance-* name that a
// user wrote, as the role spawn would create or write policies onto.
var ErrSpawnInstanceRoleReserved = errors.New("the " + instancerole.NamePrefix + "* role names are reserved for the roles spawn names itself")

// hasNamePrefix reports whether name starts with prefix, ignoring case, as IAM
// does when it matches names.
func hasNamePrefix(name, prefix string) bool {
	return len(name) >= len(prefix) && strings.EqualFold(name[:len(prefix)], prefix)
}

// IsSporedName reports whether name is in the shared spored identity's
// family (SporedNamePrefix), ignoring case.
func IsSporedName(name string) bool {
	return hasNamePrefix(name, SporedNamePrefix)
}

// ownRoleHint is the end of every refusal: what to do instead.
const ownRoleHint = "Name a role for this launch that is yours alone (--iam-role <your-job>-role), or leave --iam-role " +
	"out and spawn names a " + instancerole.NamePrefix + "<hash> role after --iam-policy, --iam-policy-file, " +
	"--iam-managed-policies, --s3-read or --s3-write. To attach an existing instance profile without changing it, " +
	"use --instance-profile"

// SporedRoleReservedError is the refusal of role, named by source, because it
// is in the spored-* family.
func SporedRoleReservedError(source, role string) error {
	return fmt.Errorf("%s %q: %w (%s, in %s, is the role every spored instance in the account runs on): "+
		"spawn would write this launch's policies onto a role of that name, for every instance using it. %s",
		source, role, ErrSporedRoleReserved, SporedRoleName, SporedInstanceProfileName, ownRoleHint)
}

// SpawnInstanceRoleReservedError is the refusal of role, named by source,
// because it is in the spawn-instance-* family.
func SpawnInstanceRoleReservedError(source, role string) error {
	return fmt.Errorf("%s %q: %w (%s<hash> for a set of policies, %s<hash> for a pool, %s for apps): "+
		"spawn would write this launch's policies onto a role other launches use, and the idle-role sweep "+
		"deletes a role in this family once it is unused, which it never does to a role you name. %s",
		source, role, ErrSpawnInstanceRoleReserved, instancerole.NamePrefix, instancerole.PoolWorkerPrefix,
		AppRoleName, ownRoleHint)
}

// CheckCallerRoleName refuses role, a name a user wrote (source says where,
// "--iam-role"), as the role CreateOrGetInstanceProfile would create or write
// policies onto: a spored-* name (ErrSporedRoleReserved), a nested-spawn role
// (ErrNestedSpawnRoleReserved) or any other spawn-instance-* name
// (ErrSpawnInstanceRoleReserved). "" (spawn names the role) and any other name
// are nil. No AWS call.
func CheckCallerRoleName(source, role string) error {
	switch {
	case IsSporedName(role):
		return SporedRoleReservedError(source, role)
	case hasNamePrefix(role, NestedSpawnRolePrefix):
		return NestedSpawnRoleReservedError(source, role,
			"spawn creates or rewrites the grants of a role named here, and a nested-spawn role's are fixed so they can be audited")
	case hasNamePrefix(role, instancerole.NamePrefix):
		return SpawnInstanceRoleReservedError(source, role)
	}
	return nil
}
